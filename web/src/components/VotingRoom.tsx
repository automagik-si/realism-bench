import "../styles/vote.css";
import { useCallback, useEffect, useRef, useState, type ReactNode, type VideoHTMLAttributes } from "react";
import type { Ballot } from "../ballot.ts";
import { pressPlay, watchedEnough } from "../ballot.ts";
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
  /** Offered when a film does not load. */
  onSkip: () => void;
  onKey: (key: string, open: boolean) => void;
  /** Said to screen readers when it changes. */
  status: string;
  /** The answers, then the result. "open" says whether voting is possible. */
  children: (open: boolean) => ReactNode;
}

function wantsCalm(): boolean {
  const saveData = (navigator as { connection?: { saveData?: boolean } }).connection?.saveData;
  return Boolean(saveData) || window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

/**
 * The page for everything a visitor judges with their own eyes: a question, one or two films as
 * large as the window allows, and the answers below them. It knows nothing about the vote itself.
 */
export function VotingRoom({ title, note, tools, round, films, onSkip, onKey, status, children }: Props) {
  const videos = useRef<(HTMLVideoElement | null)[]>([]);
  const heading = useRef<HTMLHeadingElement>(null);
  const stage = useRef<HTMLDivElement>(null);
  const started = useRef(new Set<number>());
  const [calm] = useState(wantsCalm);
  const [playing, setPlaying] = useState(false);
  const [watched, setWatched] = useState<number[]>([]);
  const [broken, setBroken] = useState<number[]>([]);
  const [tries, setTries] = useState<Record<number, number>>({});
  const open = films.every((f, i) => f.src && watched.includes(i)) && broken.length === 0;

  const mounted = useRef(false);
  useEffect(() => {
    started.current.clear();
    setWatched([]);
    setPlaying(false);
    setBroken([]);
    setTries({});
    if (mounted.current && !round) {
      // The button that was pressed is gone.
      if (document.activeElement === document.body) heading.current?.focus({ preventScroll: true });
      if ((stage.current?.getBoundingClientRect().top ?? 0) < 0) stage.current?.scrollIntoView();
    }
    mounted.current = true;
  }, [round]);

  // A film that did not load is not there.
  const live = useCallback(() => videos.current.filter((v) => v !== null), []);
  const each = useCallback((what: (v: HTMLVideoElement) => void) => live().forEach(what), [live]);
  const look = useCallback(() => setPlaying(live().some((v) => !v.paused)), [live]);
  useEffect(look, [look, broken]);

  const play = useCallback(
    (at: number) => {
      each((v) => {
        if (Math.abs(v.currentTime - at) > 0.05) v.currentTime = at;
        v.play().catch(() => {});
      });
    },
    [each],
  );

  const toggle = useCallback(() => {
    if (!live().length) return;
    const act = pressPlay(live());
    if (act === "pause") each((v) => v.pause());
    else play(act.from);
  }, [live, each, play]);

  const fail = (i: number) => setBroken((b) => (b.includes(i) ? b : [...b, i]));

  /** The film that loaded first goes back to where the other one starts, so that they run together. */
  function together(i: number) {
    if (started.current.has(i)) return;
    started.current.add(i);
    if (films.length < 2 || started.current.size < films.length) return;
    const at = Math.min(...videos.current.map((v) => v?.currentTime ?? 0));
    each((v) => {
      if (v.currentTime - at > 0.05) v.currentTime = at;
    });
  }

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

      <div ref={stage} className={films.length > 1 ? "vote-films two" : "vote-films"}>
        {films.map((film, i) => (
          <figure key={i}>
            {!film.src ? (
              <div className="frame frame-missing">Loading</div>
            ) : broken.includes(i) ? (
              <div className="frame vote-broken" role="alert">
                <p>{films.length > 1 ? `${film.label} did not load.` : "The film did not load."}</p>
                <div className="buttons">
                  <button
                    type="button"
                    className="button"
                    onClick={() => {
                      started.current.delete(i);
                      setBroken((b) => b.filter((n) => n !== i));
                      setTries((t) => ({ ...t, [i]: (t[i] ?? 0) + 1 }));
                    }}
                  >
                    Try again
                  </button>
                  <button type="button" className="button quiet" onClick={onSkip}>{films.length > 1 ? "Show other films" : "Show another film"}</button>
                </div>
              </div>
            ) : (
              <Film
                key={`${round} ${tries[i] ?? 0}`}
                src={film.src}
                label={`${film.label}. It has no sound.`}
                autoPlay={!calm}
                hold={(v) => (videos.current[i] = v)}
                onClick={toggle}
                onPlay={look}
                onPause={look}
                onPlaying={() => together(i)}
                onTimeUpdate={(e) => {
                  if (!watched.includes(i) && watchedEnough(e.currentTarget.currentTime, e.currentTarget.duration)) setWatched((w) => (w.includes(i) ? w : [...w, i]));
                }}
                onError={() => fail(i)}
                onStuck={() => fail(i)}
              />
            )}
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
      <p className="sr" aria-live="polite">{status || (open ? "You can answer now." : "")}</p>
    </div>
  );
}

type FilmProps = VideoHTMLAttributes<HTMLVideoElement> & { src: string; label: string; hold: (v: HTMLVideoElement | null) => void; onStuck: () => void };

/** So long may a film that should play receive nothing at all. */
const STUCK_MS = 15_000;

function Film({ src, label, hold, onStuck, ...events }: FilmProps) {
  const video = useRef<HTMLVideoElement>(null);
  const stuck = useRef(onStuck);
  stuck.current = onStuck;
  // A connection that hangs raises no error in the browser, so the film would wait for ever.
  useEffect(() => {
    const v = video.current;
    if (!v) return;
    let last = Date.now();
    const alive = () => (last = Date.now());
    const signs = ["progress", "loadedmetadata", "timeupdate", "play"];
    signs.forEach((s) => v.addEventListener(s, alive));
    const timer = window.setInterval(() => {
      // A film that waits to start by itself still counts as paused.
      const wanted = !v.paused || v.autoplay;
      if (!wanted || document.hidden || v.readyState >= HTMLMediaElement.HAVE_FUTURE_DATA) alive();
      else if (Date.now() - last > STUCK_MS) stuck.current();
    }, 1000);
    return () => {
      window.clearInterval(timer);
      signs.forEach((s) => v.removeEventListener(s, alive));
    };
  }, []);
  useEffect(() => {
    const v = video.current;
    if (!v) return;
    if (!v.getAttribute("src")) v.src = src;
    hold(v);
    return () => {
      hold(null);
      // Without this the browser goes on loading a film that is no longer on the page.
      v.removeAttribute("src");
      v.load();
    };
  }, []);
  return <video ref={video} src={src} aria-label={label} preload="auto" loop muted playsInline {...events} />;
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
