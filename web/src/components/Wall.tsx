import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import type { Moment } from "./MomentPicker";
import { frameAt, sceneOf, timecode } from "../scenes.ts";
import type { LeaderboardRow } from "../types";
import { effortText, judgeWord, missingPicture, modelName, orderText, severalJudges } from "../plain.ts";
import { sceneJudge } from "../values.ts";
import { MOST_FILMS, MOST_FILMS_PHONE, pickTiles, type Reel } from "../wallFilms.ts";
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
  /** The films play here, if mounted is true. Without it, all pictures are stills. */
  reel?: Reel | null;
  mounted?: boolean;
  /** Changes when a film that could not be played shall be tried again. */
  tries?: number;
  /** The stop that the films are near now. Pictures without a film follow them there. */
  passed?: number | null;
  /** The variants that wait until all is true, by system_key. Phones also wait with whatever comes after PHONE_TILES. */
  folded?: ReadonlySet<string>;
  all: boolean;
  onAll: () => void;
  onOpen: (index: number) => void;
}

const NONE: ReadonlySet<string> = new Set();

/** How many pictures a phone shows before it is asked for the others. The same number is in room.css. */
export const PHONE_TILES = 8;
export const PHONE = "(max-width: 639px)";

/** The same second of the same scene, from every model, in the order of the list. */
export function Wall({ rows, shown, folded = NONE, all, onAll, onOpen, reel, mounted = false, tries = 0, passed = null }: Props) {
  const list = useRef<HTMLUListElement>(null);
  const films = usePicked(list, reel ?? null, `${rows?.length}|${all}|${shown.scene.id}`);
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
    </p>
    <ul className={all ? "wall all" : "wall"} ref={list}>
      {rows.map((row, i) => {
        if (!all && folded.has(row.system_key)) return null;
        const scene = sceneOf(row, shown.scene.id);
        const name = modelName(row);
        const judged = sceneJudge(scene);
        return (
          <li key={row.system_key} className="tile" data-tile={row.system_key} data-film={scene?.tile_film_url ? "" : undefined}>
            <button type="button" onClick={() => onOpen(i)}>
              <Picture
                film={mounted && films.includes(row.system_key) ? scene?.tile_film_url : undefined}
                reel={reel}
                tries={tries}
                shot={scene?.screenshot_url}
                shown={shown}
                stop={passed ?? shown.stop}
                name={name}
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

/** The tiles that get a film, by system_key: only those that have one. Scrolling, more tiles, another scene and a turned phone change them. */
function usePicked(list: React.RefObject<HTMLUListElement | null>, reel: Reel | null, tiles: string): string[] {
  const [picked, setPicked] = useState<string[]>([]);
  const inView = reel?.inView;
  useEffect(() => {
    if (!inView || !list.current) return setPicked([]);
    let timer = 0;
    const look = (first: boolean) => {
      timer = 0;
      const top = document.querySelector(".room-controls")?.getBoundingClientRect().bottom ?? 0;
      const places = [...(list.current?.querySelectorAll("[data-film]") ?? [])].map((li) => {
        const box = li.getBoundingClientRect();
        return { key: (li as HTMLElement).dataset.tile ?? "", top: box.top, bottom: box.bottom };
      });
      const most = window.matchMedia(PHONE).matches ? MOST_FILMS_PHONE : MOST_FILMS;
      setPicked((was) => {
        const next = pickTiles(places, Math.max(0, top), window.innerHeight, most, was);
        // With nothing in view the films wait where they are, for when the visitor comes back. Those of other tiles do not.
        return (!next.length && !first) || next.join() === was.join() ? was : next;
      });
      inView(places.some((p) => p.bottom > p.top && p.bottom > 0 && p.top < window.innerHeight));
    };
    const later = () => (timer ||= window.setTimeout(look, 150, false));
    look(true);
    window.addEventListener("scroll", later, { passive: true });
    window.addEventListener("resize", later);
    return () => {
      window.clearTimeout(timer);
      window.removeEventListener("scroll", later);
      window.removeEventListener("resize", later);
    };
  }, [list, inView, tiles]);
  return picked;
}

interface PictureProps {
  film?: string;
  reel?: Reel | null;
  tries: number;
  shot?: string;
  shown: Moment;
  /** The stop to show while there is no film. */
  stop: number;
  name: string;
  eager: boolean;
  missing: string;
}

/** A still, and over it the film as soon as it really runs. */
function Picture({ film, reel, tries, shot, shown, stop, name, eager, missing }: PictureProps) {
  const [runs, setRuns] = useState("");
  const [gone, setGone] = useState("");
  const now = `${tries} ${film}`;
  // A film that could not be played gets another chance when it comes back.
  useEffect(() => () => setGone(""), [film]);
  const on = Boolean(film) && runs === film;
  // Under a film the still stays as it is: nobody sees it, and a new one would have to be loaded.
  const under = useRef(stop);
  if (!on) under.current = stop;
  return (
    <span className="tile-picture">
      <Frame
        src={frameAt(shot, under.current)}
        alt={`${shown.scene.name}${on ? "" : ` at ${timecode(shown.scene.stops[under.current])}`}, made by ${name}`}
        sizes={WALL_SIZES}
        eager={eager}
        missing={missing}
      />
      {film && reel && gone !== now && <Film key={film} src={film} join={reel.join} on={on} onRuns={setRuns} onGone={() => setGone(now)} />}
    </span>
  );
}

function Film({ src, join, on, onRuns, onGone }: { src: string; join: Reel["join"]; on: boolean; onRuns: (src: string) => void; onGone: () => void }) {
  const video = useRef<HTMLVideoElement>(null);
  const lost = useRef(onGone);
  lost.current = onGone;
  const start = useCallback(
    (v: HTMLVideoElement) => {
      let here = true;
      const show = () => here && onRuns(src);
      v.src = src;
      const leave = join(
        v,
        // Its first picture has to be painted before it may cover the still.
        () => (v.requestVideoFrameCallback ? v.requestVideoFrameCallback(show) : show()),
        () => lost.current(),
      );
      return () => {
        here = false;
        leave();
        onRuns("");
        // Without this the browser goes on loading it.
        v.removeAttribute("src");
        v.load();
      };
    },
    [src, join, onRuns],
  );
  // At once, so that a tap that brings the film can also start it.
  useLayoutEffect(() => start(video.current!), [start]);
  return <video ref={video} className={on ? "tile-film on" : "tile-film"} muted playsInline preload="auto" disablePictureInPicture disableRemotePlayback tabIndex={-1} aria-hidden="true" />;
}
