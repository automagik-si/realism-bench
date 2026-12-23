/**
 * Plays the many small films of the wall in step. In the votes together.ts makes two films wait for
 * each other. Here a slow film must never hold up the others, so the rules are different:
 *
 * There is one clock, `at`: the film that is furthest leads it. Each film follows it for itself, and is
 * in one of four phases:
 *
 *   new      the browser knows nothing of it yet
 *   waiting  sent to the second `aim`. It starts when it has data and the clock comes by
 *   playing  a small distance to the clock is closed by speed. More than CATCH_S: it is sent ahead again
 *   refused  the browser wants a tap first
 *
 * A jump, the loop, play and the return to the tab are the same thing: jump() stops the clock for a
 * moment and sends every film there. Nothing is counted against a film. It leaves only if it breaks or
 * gets no data at all for 15 seconds, and whoever added it may add it again.
 */
import type { TogetherState } from "./together.ts";

export interface WallPlayer {
  readonly state: TogetherState;
  readonly at: number;
  /** One more film. inStep is called when it first runs, gone when it cannot be played and has left. */
  add(v: HTMLVideoElement, inStep?: () => void, gone?: () => void): void;
  remove(v: HTMLVideoElement): void;
  /** From where the clock is. Call it straight from a tap, or phones may refuse. */
  play(): void;
  pause(): void;
  seek(to: number): void;
  /** Asks covered() at once, and not only at the next tick. */
  look(): void;
  stop(): void;
}

interface Options {
  autoplay?: boolean;
  /** Nobody can see the films. Then they wait. It is asked again and again. */
  covered?: () => boolean;
  onChange?: (state: TogetherState) => void;
  /** About ten times a second while the films play. */
  onTime?: (at: number, length: number) => void;
}

const TICK_MS = 100;
/** So long the clock waits for a film that is not ready, at the first start and at a jump. */
const FIRST_MS = 1500;
const JUMP_MS = 400;
/** Closer than this is the same frame. */
const CLOSE_S = 0.006;
/** A small distance is closed so gently that nobody sees it, a larger one at up to half more speed. */
const SMALL_S = 0.07;
const GENTLE = 0.08;
const BRISK = 0.5;
/** A film further behind the clock than this is sent ahead of it, by a bit more than it needed the last time. */
const CATCH_S = 1;
const LEAD_S = 0.5;
const MAX_LEAD_S = 4;
/** A film that has not moved for so long does not lead the clock. It may take longer to get going. */
const STILL_MS = 300;
const START_MS = 400;
/** iPhones load a film only once play() was called, and then say that they are idle. Others are just slow. */
const NUDGE_IDLE_MS = 250;
const NUDGE_MS = 2500;
/** 15 seconds. Ticks, because the time goes on while a computer sleeps. */
const DEAD_TICKS = 15_000 / TICK_MS;

const NETWORK_EMPTY = 0;
const NETWORK_IDLE = 1;
const HAVE_METADATA = 1;
const HAVE_FUTURE_DATA = 3;
const HAVE_ENOUGH_DATA = 4;

interface Film {
  v: HTMLVideoElement;
  phase: "new" | "waiting" | "playing" | "refused";
  /** Where it waits for the clock. Infinity: at 0, for the next round. */
  aim: number;
  /** When it was sent there, and how many ms it needed the last time. */
  asked: number;
  took: number;
  nudged: boolean;
  /** Where it was last seen, and when it last moved. */
  at: number;
  moved: number;
  /** Ticks without any data. */
  quiet: number;
  ran: boolean;
  inStep?: () => void;
  gone?: () => void;
  off: (() => void)[];
}

export function playWall({ autoplay = false, covered, onChange, onTime }: Options = {}): WallPlayer {
  let films: Film[] = [];
  let at = 0;
  let wanted = autoplay;
  let state: TogetherState = "ready";
  /** The clock stands since then, for these films. */
  let hold: { since: number; films: Film[] } | null = { since: Date.now(), films: [] };
  let asleep = false;
  let stopped = false;
  let ran = false; // any film
  let moved = Date.now(); // any film
  let taps = 0; // a refusal from before the last tap is old news
  let timer: ReturnType<typeof setInterval> | undefined;

  const hidden = () => (typeof document !== "undefined" && document.hidden) || Boolean(covered?.());
  const over = ({ v }: Film) => v.ended || (v.duration > 0 && v.currentTime >= v.duration - 0.02);
  const length = () => Math.max(0, ...films.map(({ v }) => (Number.isFinite(v.duration) ? v.duration : 0)));
  const has = ({ v }: Film, data: number) => !v.seeking && v.readyState >= data;
  const ready = (f: Film) => f.phase !== "new" && f.phase !== "refused" && (has(f, HAVE_FUTURE_DATA) || (has(f, HAVE_METADATA) && over(f)));

  function tell(next: TogetherState) {
    if (next === state || stopped) return;
    state = next;
    onChange?.(state);
  }

  function rest({ v }: Film) {
    if (!v.paused) v.pause();
    if (v.playbackRate !== 1) v.playbackRate = 1;
  }

  function send(f: Film, aim: number) {
    f.phase = "waiting";
    f.aim = aim;
    f.asked = Date.now();
    f.nudged = false;
    rest(f);
    const to = aim === Infinity ? 0 : Math.min(aim, f.v.duration || aim);
    if (Math.abs(f.v.currentTime - to) > CLOSE_S) f.v.currentTime = to;
  }

  function sendAhead(f: Film) {
    const to = at + Math.min(MAX_LEAD_S, Math.max(LEAD_S, (f.took * 1.5) / 1000));
    send(f, to < f.v.duration - LEAD_S ? to : Infinity);
  }

  function jump(to: number) {
    at = to;
    hold = { since: Date.now(), films: films.filter((f) => f.phase === "playing") };
    for (const f of films) if (f.phase === "waiting" || f.phase === "playing") send(f, at);
    look();
  }

  function start(f: Film) {
    f.phase = "playing";
    f.at = f.v.currentTime;
    f.moved = Date.now() + START_MS;
    if (!over(f)) call(f); // play() would send a film that is over back to its beginning
  }

  function call(f: Film) {
    const mine = taps;
    f.v.play().catch((why: { name?: string }) => {
      // Our own pause() also ends a play() that has not begun. That is no refusal.
      if (stopped || !wanted || mine !== taps || !films.includes(f) || why?.name !== "NotAllowedError") return;
      f.phase = "refused";
      rest(f);
      // Phones want a tap for each film. One that came after the tap does not stop those that play.
      if (ran && films.some((o) => o.phase !== "refused")) return;
      halt("blocked");
    });
  }

  function halt(why: TogetherState) {
    wanted = false;
    sleep();
    tell(why);
  }

  function sleep() {
    asleep = true;
    for (const f of films) {
      if (f.phase === "playing") f.phase = "waiting";
      rest(f);
    }
  }

  /** The rules. It may be called at any time, and is after every bit of news from a film. */
  function look() {
    if (stopped) return;
    for (const f of films) {
      if (f.phase !== "new" || f.v.readyState < HAVE_METADATA) continue;
      if (hold || !wanted) send(f, at);
      else sendAhead(f);
    }
    if (!wanted || !films.length) return;
    if (hidden()) {
      if (!asleep) sleep();
      if (state === "loading" || state === "waiting") tell("ready");
      return;
    }
    if (asleep) {
      asleep = false;
      moved = Date.now();
      for (const f of films) f.quiet = 0; // nothing had to arrive
      return jump(at);
    }
    if (films.every((f) => f.phase === "refused")) return halt("blocked"); // those that played have left
    const now = Date.now();
    if (hold) {
      const late = now - hold.since > (ran ? JUMP_MS : FIRST_MS);
      const those = hold.films.filter((f) => films.includes(f) && f.phase !== "refused");
      const needed = those.length ? those : films.filter((f) => f.phase !== "refused");
      const enough = (f: Film) => ready(f) && (ran || late || over(f) || has(f, HAVE_ENOUGH_DATA));
      if (!needed.every(enough) && !(late && films.some(ready))) return;
      hold = null;
    }

    // The clock.
    const playing = films.filter((f) => f.phase === "playing");
    for (const f of playing) {
      if (f.v.currentTime === f.at) continue;
      f.at = f.v.currentTime;
      f.moved = Math.max(f.moved, now);
      moved = now;
      ran = true;
      tell("playing");
      if (!f.ran) (f.ran = true), f.inStep?.();
    }
    const going = playing.filter((f) => !over(f) && now - f.moved < STILL_MS);
    if (going.length) at = Math.max(...going.map((f) => f.v.currentTime));
    else if (playing.some(over)) return jump(0);
    else {
      // Nobody moves. If one stands ready further on, all go on from there.
      const there = films.filter((f) => f.phase === "waiting" && ready(f));
      if (there.length) at = Math.max(at, Math.min(...there.map((f) => f.aim)));
      else if (playing.some((f) => ready(f) && now - f.moved > NUDGE_MS)) return jump(at); // a decoder that hangs
    }
    if (length() && at >= length() - 0.02) return jump(0);

    for (const f of films) {
      const { v } = f;
      if (f.phase === "waiting" && ready(f)) {
        if (f.asked) (f.took = now - f.asked), (f.asked = 0);
        if (!v.paused) v.pause(); // it was only nudged
        if (at < f.aim - TICK_MS / 2000) continue;
        if (at - v.currentTime > CATCH_S && !over(f)) sendAhead(f);
        else start(f);
      } else if (f.phase === "playing" && !over(f)) {
        const off = v.currentTime - at;
        if (off < -CATCH_S) {
          sendAhead(f);
          continue;
        }
        const most = Math.abs(off) > SMALL_S ? BRISK : GENTLE;
        const rate = Math.abs(off) < CLOSE_S / 2 ? 1 : 1 - Math.max(-most, Math.min(most, off * 4));
        if (Math.abs(v.playbackRate - rate) > 0.004 || (rate === 1 && v.playbackRate !== 1)) v.playbackRate = rate;
      }
    }
  }

  function tick() {
    look();
    if (!wanted || stopped || asleep) return;
    const now = Date.now();
    if (now - moved > STILL_MS + START_MS) tell(ran ? "waiting" : "loading");
    else if (!hold) onTime?.(at, length());
    for (const f of [...films]) {
      if (ready(f) || f.phase === "refused") {
        f.quiet = 0;
        continue;
      }
      // Without an address it is still on its way to us.
      if (f.v.networkState === NETWORK_EMPTY) f.quiet = 0;
      else if (++f.quiet > DEAD_TICKS) lose(f);
      else if (f.phase !== "playing" && !f.nudged && now - f.asked > (f.v.networkState === NETWORK_IDLE ? NUDGE_IDLE_MS : NUDGE_MS)) {
        f.nudged = true;
        call(f);
      }
    }
  }

  function leave(f: Film) {
    films = films.filter((o) => o !== f);
    f.off.forEach((off) => off());
    rest(f);
    // Not at once: a scroll takes films away and then brings others.
    if (films.length) return queueMicrotask(look);
    clearInterval(timer);
    timer = undefined;
    if (wanted) tell("ready");
  }

  function lose(f: Film) {
    if (stopped || !films.includes(f)) return;
    leave(f);
    if (!films.length) tell("failed");
    f.gone?.();
  }

  const on = (target: EventTarget, name: string, act: () => void, off: (() => void)[]) => {
    target.addEventListener(name, act);
    off.push(() => target.removeEventListener(name, act));
  };
  const unlisten: (() => void)[] = [];
  if (typeof document !== "undefined") {
    on(document, "visibilitychange", look, unlisten);
    // Any tap is a new chance for the films that the browser refused.
    on(document, "click", () => {
      if (!wanted || hidden() || !films.some((f) => f.phase === "refused")) return;
      taps++;
      for (const f of films) if (f.phase === "refused") (f.phase = "new"), f.v.play().catch(() => {});
      look();
    }, unlisten);
  }
  if (typeof window !== "undefined") on(window, "pageshow", look, unlisten);

  const player: WallPlayer = {
    get state() {
      return state;
    },
    get at() {
      return at;
    },
    add(v, inStep, gone) {
      if (stopped) return;
      const now = Date.now();
      const f: Film = { v, phase: "new", aim: 0, asked: now, took: 0, nudged: false, at: v.currentTime, moved: now, quiet: 0, ran: false, inStep, gone, off: [] };
      if (!films.length) {
        moved = now;
        hold = { since: now, films: [] };
        if (wanted) tell("loading");
        timer = setInterval(tick, TICK_MS);
      }
      films.push(f);
      v.loop = false; // each film would go back on its own
      for (const name of ["loadedmetadata", "loadeddata", "canplay", "canplaythrough", "seeked", "progress"]) {
        on(v, name, () => {
          f.quiet = 0;
          look();
        }, f.off);
      }
      on(v, "ended", look, f.off);
      on(v, "error", () => lose(f), f.off);
      // Somebody else paused it: a headset, the system. Then all of them pause.
      on(v, "pause", () => f.phase === "playing" && v.paused && !over(f) && !hidden() && player.pause(), f.off);
      // Not at once: those that are added together start together.
      queueMicrotask(() => (v.error ? lose(f) : look()));
    },
    remove(v) {
      const f = films.find((o) => o.v === v);
      if (f && !stopped) leave(f);
    },
    play() {
      if (stopped) return;
      taps++;
      wanted = true;
      asleep = false;
      moved = Date.now();
      for (const f of films) {
        // Phones may load a film, and let it play later, only if play() is called during the tap.
        if (state !== "playing") f.v.play().catch(() => {});
        if (f.phase === "refused") f.phase = "new";
      }
      jump(at);
    },
    pause() {
      if (!stopped) halt("paused");
    },
    seek(to) {
      if (!stopped) jump(to);
    },
    look,
    stop() {
      if (stopped) return;
      films.forEach(rest);
      stopped = true;
      clearInterval(timer);
      [...unlisten, ...films.flatMap((f) => f.off)].forEach((off) => off());
    },
  };
  return player;
}
