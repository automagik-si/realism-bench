/**
 * Films that play as one, for React. Example:
 *
 *   const show = useTogether([pair.side_a.video_url, pair.side_b.video_url], {
 *     whole: pair.light,     // light clips are loaded completely first, so nothing stalls
 *     autoplay: true,        // false with reduced motion or data saver
 *     onTime: (at, length) => { ... },   // ten times a second; does not re-render
 *   });
 *   <video ref={show.hold(0)} muted playsInline /> <video ref={show.hold(1)} muted playsInline />
 *   {show.state === "loading" && <Line value={show.loaded} />}
 *   {show.state === "blocked" && <button onClick={() => show.play()}>Tap to play</button>}
 *
 * The number of films stays the same as long as the component lives; an address may be "" while it
 * is not known. New addresses in the same <video> elements are the next films. Keep the elements:
 * a phone that asked for one tap then plays the following films without another one.
 * preloadFilms([...]) in filmLoads.ts fetches the next films in the background; the hook finds them.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { dropFilm, loadFilm, type FilmLoad } from "./filmLoads.ts";
import { playTogether, type Together, type TogetherState } from "./together.ts";

export interface UseTogetherOptions {
  autoplay: boolean;
  /** Load each film completely before the start. Only for light clips. */
  whole: boolean;
  /** Something lies over the films, such as a menu: they wait until it is gone, also those that come in the meantime. */
  covered?: boolean;
  onTime?: (at: number, length: number) => void;
}

export interface Show {
  hold: (i: number) => (v: HTMLVideoElement | null) => void;
  state: TogetherState;
  /** How much of all films is there, 0 to 1. Reaches 1 no later than the start. */
  loaded: number;
  /** Films that did not load. The others wait. */
  failed: number[];
  play: (from?: number) => void;
  pause: () => void;
  toggle: () => void;
  seek: (to: number) => void;
  /** Loads the films that failed again, and starts over. */
  retry: () => void;
}

type Now = Pick<Show, "state" | "loaded" | "failed"> & { key: string };
const LOADING: Omit<Now, "key"> = { state: "loading", loaded: 0, failed: [] };

export function useTogether(urls: string[], { autoplay, whole, covered = false, onTime }: UseTogetherOptions): Show {
  const videos = useRef<(HTMLVideoElement | null)[]>([]);
  const show = useRef<Together | null>(null);
  const keep = useRef(false);
  const time = useRef(onTime);
  time.current = onTime;
  const cover = useRef(covered);
  cover.current = covered;
  const key = urls.join("\n");
  const [now, setNow] = useState<Now>({ key, ...LOADING });
  const [tries, setTries] = useState(0);
  // With new addresses the films are loading at once, not only after the effect below.
  const { state, loaded, failed } = now.key === key ? now : LOADING;

  useEffect(() => {
    const set = (change: Partial<Now>) => setNow((was) => ({ ...was, ...change }));
    const more = (share: number) => setNow((was) => (share > was.loaded ? { ...was, loaded: share } : was));
    setNow({ key, ...LOADING });
    const films = videos.current.slice(0, urls.length) as HTMLVideoElement[];
    if (!urls.every(Boolean) || !films.every(Boolean)) return;
    let gone = false;

    const together = playTogether(films, {
      autoplay,
      covered: () => cover.current,
      onChange(next) {
        if (next === "failed") set({ state: next, failed: together.failed });
        else set(next === "loading" ? { state: next } : { state: next, loaded: 1 });
      },
      onTime: (at, length) => time.current?.(at, length),
    });
    show.current = together;

    const loads = whole ? urls.map((u) => loadFilm(u)) : [];
    const progress = () => !gone && more(Math.round((whole ? wholeShare(loads) : streamShare(films)) * 100) / 100);
    if (whole) {
      loads.forEach((load, i) => {
        load.onProgress = progress;
        load.src.then(
          (src) => !gone && (films[i].src = src),
          () => !gone && together.fail(i),
        );
      });
      progress();
    } else {
      films.forEach((v, i) => ((v.preload = "auto"), (v.src = urls[i])));
    }
    const timer = whole ? 0 : window.setInterval(progress, 250);

    return () => {
      gone = true;
      window.clearInterval(timer);
      together.stop();
      show.current = null;
      for (const v of films) {
        // Without this the old picture stays, and the browser goes on loading it.
        v.removeAttribute("src");
        v.load();
      }
      if (whole && !keep.current) urls.forEach(dropFilm);
      keep.current = false;
    };
  }, [key, whole, autoplay, tries]);
  useEffect(() => show.current?.look(), [covered]);

  const refs = useMemo(() => urls.map((_, i) => (v: HTMLVideoElement | null) => void (videos.current[i] = v)), [urls.length]);
  return {
    hold: useCallback((i: number) => refs[i], [refs]),
    state,
    loaded,
    failed,
    play: useCallback((from?: number) => show.current?.play(from), []),
    pause: useCallback(() => show.current?.pause(), []),
    toggle: useCallback(() => show.current?.toggle(), []),
    seek: useCallback((to: number) => show.current?.seek(to), []),
    retry: useCallback(() => {
      // The films that did load are kept. One that loaded and could not be played is loaded again.
      keep.current = true;
      show.current?.failed.forEach((i) => dropFilm(now.key.split("\n")[i]));
      setTries((n) => n + 1);
    }, [now.key]),
  };
}

function wholeShare(loads: FilmLoad[]): number {
  const size = loads.reduce((n, l) => n + l.size, 0);
  return loads.every((l) => l.size) ? loads.reduce((n, l) => n + l.got, 0) / size : 0;
}

function streamShare(films: HTMLVideoElement[]): number {
  const share = films.map((v) => (v.duration > 0 && v.buffered.length ? v.buffered.end(v.buffered.length - 1) / v.duration : 0));
  return share.reduce((a, b) => a + b, 0) / share.length;
}
