/**
 * The films on the wall of the home page. Each tile film is tiny (web/tile.mp4), and only pictures on
 * the screen get one. together.ts plays them in step. Here is what the wall adds: which tiles get a
 * film, and one group of films for each scene. docs/rfc-wall-films.md explains the numbers.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { playTogether, type Together, type TogetherState } from "./together.ts";

/** So many films play at once. Phones have few decoders, and 6 is what a good Android phone must have. */
export const MOST_FILMS = 20;
export const MOST_FILMS_PHONE = 6;
/** So long the first films wait for slower ones, in ms. */
const PATIENCE_MS = 1500;

/** The visitor's browser asks for less data. */
export function savesData(): boolean {
  return Boolean((globalThis.navigator as { connection?: { saveData?: boolean } } | undefined)?.connection?.saveData);
}

/** Films start by themselves, unless the visitor's settings ask for less motion or less data. */
export function startsByItself(): boolean {
  return typeof window !== "undefined" && !window.matchMedia("(prefers-reduced-motion: reduce)").matches && !savesData();
}

export interface Place {
  key: string;
  top: number;
  bottom: number;
}

/**
 * Which tiles get a film: those with at least half of their height between top and bottom, nearest
 * to the middle first. A tile that has one keeps it a little longer, so that a small scroll changes
 * nothing. The answer is in the order of the tiles.
 */
export function pickTiles(tiles: Place[], top: number, bottom: number, most: number, has: readonly string[] = []): string[] {
  const middle = (top + bottom) / 2;
  const away = (t: Place) => Math.abs((t.top + t.bottom) / 2 - middle) - (has.includes(t.key) ? (t.bottom - t.top) / 2 : 0);
  const seen = tiles.filter((t) => Math.min(t.bottom, bottom) - Math.max(t.top, top) >= (t.bottom - t.top) / 2 && t.bottom > t.top);
  const picked = new Set([...seen].sort((a, b) => away(a) - away(b)).slice(0, most).map((t) => t.key));
  return tiles.filter((t) => picked.has(t.key)).map((t) => t.key);
}

/** The stop of a scene nearest to a second of its film. */
export function nearestStop(stops: number[], at: number): number {
  return stops.reduce((best, t, i) => (Math.abs(t - at) < Math.abs(stops[best] - at) ? i : best), 0);
}

export interface Reel {
  state: TogetherState;
  /** Adds the film of a tile, which already has its address. Returns what takes it away again. */
  join: (v: HTMLVideoElement, inStep: () => void, gone: () => void) => () => void;
  /** Whether any picture of the wall is on the screen. */
  inView: (yes: boolean) => void;
  play: () => void;
  pause: () => void;
  seek: (to: number) => void;
  /** Forgets where the films were. The next ones begin at from. */
  end: () => void;
}

interface Options {
  /** A new scene is a new group of films, which begins at the second from. */
  scene: string;
  from: number;
  wanted: boolean;
  /** Something lies over the wall. */
  covered: boolean;
  onState: (state: TogetherState) => void;
  onTime: (at: number, length: number) => void;
}

export function useReel(options: Options): Reel {
  const now = useRef(options);
  now.current = options;
  const group = useRef<{ scene: string; show: Together } | null>(null);
  const away = useRef(false);
  const [state, setState] = useState<TogetherState>("loading");

  const join = useCallback<Reel["join"]>((v, inStep, gone) => {
    const { scene, from, wanted } = now.current;
    if (group.current?.scene !== scene || group.current.show.state === "failed") {
      group.current?.show.stop();
      setState("loading");
      const show = playTogether([], {
        autoplay: wanted,
        patience: PATIENCE_MS,
        covered: () => now.current.covered || away.current,
        onChange: (next) => {
          setState(next);
          now.current.onState(next);
        },
        onTime: (at, length) => now.current.onTime(at, length),
      });
      show.seek(from);
      group.current = { scene, show };
    }
    const { show } = group.current;
    show.add(v, inStep, gone);
    return () => show.remove(v);
  }, []);
  const inView = useCallback((yes: boolean) => {
    away.current = !yes;
    group.current?.show.look();
  }, []);
  useEffect(() => group.current?.show.look(), [options.covered]);
  const end = useCallback(() => {
    group.current?.show.stop();
    group.current = null;
  }, []);
  useEffect(() => end, [end]);
  const play = useCallback(() => group.current?.show.play(), []);
  const pause = useCallback(() => group.current?.show.pause(), []);
  const seek = useCallback((to: number) => group.current?.show.seek(to), []);
  return useMemo(() => ({ state, join, inView, play, pause, seek, end }), [state, join, inView, play, pause, seek, end]);
}
