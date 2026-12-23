/**
 * Plays films as one: they start together, wait for each other, stay on the same frame and loop
 * together. It knows nothing about pages, votes or where the films come from.
 *
 *   const show = playTogether([videoA, videoB], { autoplay: true, onChange: (state) => ... });
 *   show.toggle(); show.seek(2); show.stop();
 *
 * Give it <video muted playsinline> elements WITHOUT the loop and autoplay attributes, and do not
 * call play(), pause() or set currentTime on them yourself. One film works too.
 * In React use useTogether.ts, which also loads the films and preloads the next ones.
 *
 * How it works: there is one way to start, gather(). It pauses every film, puts them on the same
 * moment, waits until each has enough data, and starts them in one go. The first start, a film that
 * runs out of data, the loop, a seek, a return to the tab and a large drift all go through it.
 * Between two gatherings a small drift is corrected by playing a little faster or slower.
 *
 * The wall of the home page has many films, and there one slow film must not hold up the others. It
 * sets patience, and add() and remove() films as they come into view and leave it. The votes never
 * set it: there both films always wait for each other.
 */

export type TogetherState =
  | "loading" // not every film can play through yet
  | "ready" // they can, and nobody has asked for play
  | "playing"
  | "waiting" // was playing; one film has no data, so all of them wait
  | "paused"
  | "blocked" // the browser refuses to start films by itself (low-power mode). A tap must call play()
  | "failed"; // see failed(); all films stop

export interface Together {
  /** Plays all films, from the given second or from where they are. In a "blocked" state call it straight from the tap. */
  play(from?: number): void;
  pause(): void;
  /** What a tap on a film does: pause while they play or wait, else play. */
  toggle(): void;
  seek(to: number): void;
  readonly state: TogetherState;
  /** Where the films are, in seconds, and how long the longest one is (0 while unknown). */
  readonly at: number;
  readonly length: number;
  /** The films that cannot be played, by their place in the list. */
  readonly failed: number[];
  /** Says that a film will not come, for whoever loads the films. It stops all of them. */
  fail(i: number): void;
  /** Asks covered() at once, and not only at the next tick. */
  look(): void;
  /**
   * Only with patience: one more film. It joins the others, which do not wait for it, or starts with
   * them if they have not started. inStep is called once it runs with them, gone if it cannot be
   * played. It has left by then.
   */
  add(v: HTMLVideoElement, inStep?: () => void, gone?: () => void): void;
  /** Only with patience. The others go on. */
  remove(v: HTMLVideoElement): void;
  /** Ends it. The films stay where they are, paused. */
  stop(): void;
}

export interface TogetherOptions {
  /** Start as soon as every film can play through. Default false. */
  autoplay?: boolean;
  /** Default true. */
  loop?: boolean;
  /** Something lies over the films. Then they wait, as in a hidden tab. It is asked again and again. */
  covered?: () => boolean;
  /**
   * For many films, of which one must not hold up the others: they wait this many ms for a slow one
   * and then start. A film that is late or runs dry joins them again when it can. Without this, all
   * films always wait for each other, as in the votes.
   */
  patience?: number;
  onChange?: (state: TogetherState) => void;
  /** About ten times a second while the films play. */
  onTime?: (at: number, length: number) => void;
}

const TICK_MS = 100;
/** Films closer than this start without a seek, and are left alone. */
const CLOSE_S = 0.006;
/** More than two frames apart: gather. Less: correct by speed. */
const FAR_S = 0.07;
/** How fast a drift is closed: this share of it per second, but never more than MAX_SPEED. */
const GAIN = 4;
const MAX_SPEED = 0.08;
/** A film that shows no progress for this long while it should play has run dry. */
const STILL_MS = 300;
/** Browsers need a moment to get going. Until then only the speed is corrected. */
const SETTLE_MS = 700;
/** A gathering shorter than this is not worth telling anybody. */
const QUIET_MS = 250;
/** Some phones load nothing before play() is called, and some never promise to play through. */
const NUDGE_MS = 2_500;
/** So many ticks may a film that is needed receive nothing at all: 15 seconds. The clock does not say it: it goes on while a computer sleeps. */
const DEAD_TICKS = 15_000 / TICK_MS;

/** With patience: how long all wait at a jump or at the loop, and how far ahead a late film waits for the others. */
const SHORT_MS = 400;
const LEAD_S = 0.5;
const MAX_LEAD_S = 4;
/** A film that falls behind so often, with less than CALM_MS between, is too much for this device or line. */
const MOST_FALLS = 5;
const CALM_MS = 10_000;

const NETWORK_EMPTY = 0;
const NETWORK_IDLE = 1;
const HAVE_METADATA = 1;
const HAVE_FUTURE_DATA = 3;
const HAVE_ENOUGH_DATA = 4;

interface Seen {
  /** Where the film was last seen, and when it last moved. */
  at: number;
  moved: number;
  /** Ticks without any data. */
  quiet: number;
  nudged: boolean;
  placed: boolean;
  /** When it started with the others or joined them. */
  since: number;
  /** With patience: the others play without it. It waits at aim until they come by, if aim is not null. */
  late: boolean;
  aim: number | null;
  lead: number;
  falls: number;
  told: boolean;
  inStep?: () => void;
  gone?: () => void;
  off: (() => void)[];
}

export function playTogether(list: HTMLVideoElement[], options: TogetherOptions = {}): Together {
  const { autoplay = false, loop = true, covered, patience, onChange, onTime } = options;
  const loose = patience !== undefined;
  let wanted = autoplay;
  let mode: "gathering" | "running" | "still" = "gathering";
  let everReady = false;
  let state: TogetherState = "loading";
  let stopped = false;
  let turn = 0; // answers of play() that belong to an earlier start are ignored
  let since = Date.now(); // start of the current mode
  let calmMs = SETTLE_MS; // grows when gathering does not help, so that slow phones do not stutter
  const broken = new Set<number>();
  const films: HTMLVideoElement[] = [];
  const seen: Seen[] = []; // in the order of films
  let last = 0; // where the films were when somebody last looked

  const over = (v: HTMLVideoElement) => v.ended || (v.duration > 0 && v.currentTime >= v.duration - 0.02);
  /** The films that the others wait for: all of them, but for the late ones. */
  const core = () => films.filter((_, i) => !seen[i].late);
  const running = () => core().filter((v) => !over(v));
  const where = () => {
    const left = running();
    if (loose && !core().length) return last;
    return (left.length ? Math.min(...left.map((v) => v.currentTime)) : length()) || 0;
  };
  const length = () => Math.max(0, ...films.map((v) => (Number.isFinite(v.duration) ? v.duration : 0)));
  /** The one rule: the films play when somebody wants them to, and only while nobody is kept from seeing them. */
  const hidden = () => (typeof document !== "undefined" && document.hidden) || Boolean(covered?.());
  const hasEnough = (v: HTMLVideoElement) => {
    if (v.seeking) return false;
    const patient = Date.now() - since < (loose ? patience : NUDGE_MS);
    return v.readyState >= (patient ? HAVE_ENOUGH_DATA : HAVE_FUTURE_DATA) || (v.readyState >= HAVE_METADATA && over(v));
  };

  function tell(next: TogetherState) {
    if (next === state || stopped) return;
    state = next;
    onChange?.(state);
  }

  function enter(next: typeof mode) {
    mode = next;
    since = Date.now();
  }

  function hold() {
    turn++;
    for (const v of films) {
      if (!v.paused) v.pause();
      if (v.playbackRate !== 1) v.playbackRate = 1;
    }
  }

  /**
   * Sends every film to the goal that is not there yet. One seek each: Safari and Firefox go to a
   * frame near it, or to a first frame that starts late, and asking again would never end. What is
   * left of the distance is closed by speed.
   */
  function place() {
    films.forEach((v, i) => {
      if (seen[i].late || seen[i].placed || v.readyState < HAVE_METADATA) return; // without metadata it is at 0, and check() looks again
      seen[i].placed = true;
      const to = Math.max(0, v.duration > 0 ? Math.min(goal, v.duration) : goal);
      if (Math.abs(v.currentTime - to) > CLOSE_S) v.currentTime = to;
    });
  }

  let goal = 0;
  /** Everybody to the same moment, then on together. */
  function gather(at = where()) {
    hold();
    goal = last = at;
    const alone = !core().length;
    seen.forEach((s, i) => {
      if (!s.late) s.quiet = 0;
      s.nudged = s.placed = false;
      if (s.late && (alone || hasEnough(films[i]))) s.late = false;
    });
    enter("gathering");
    place();
    check();
  }

  /** While gathering: is everybody there? */
  function check() {
    if (stopped || mode !== "gathering" || broken.size || !core().length) return;
    if (loose && wanted && !hidden() && Date.now() - since > (everReady ? Math.min(patience, SHORT_MS) : patience) && core().some(hasEnough)) {
      seen.forEach((s, i) => !s.late && !hasEnough(films[i]) && behind(i));
    }
    if (!core().every(hasEnough)) {
      if (everReady && wanted && Date.now() - since > QUIET_MS) tell("waiting");
      return;
    }
    // A nudged film has moved on, and one without metadata could not be placed before.
    if (seen.some((s) => !s.placed && !s.late)) {
      hold();
      place();
      if (!core().every(hasEnough)) return;
    }
    everReady = true;
    if (!wanted) {
      hold();
      enter("still");
      tell(state === "loading" || state === "ready" ? "ready" : state === "blocked" ? "blocked" : "paused");
    } else if (hidden()) {
      hold(); // returned() gathers again
    } else {
      start();
    }
  }

  /** iPhones load a film only once play() was called. They say so by being idle, others are just slow. */
  const nudgeAfter = (v: HTMLVideoElement) => (loose && v.networkState === NETWORK_IDLE ? QUIET_MS : NUDGE_MS);
  function nudge(v: HTMLVideoElement, s: Seen) {
    s.nudged = true;
    s.placed = false;
    const mine = turn;
    v.play().catch((why) => refused(why, mine, v));
  }

  function start() {
    const mine = ++turn;
    enter("running");
    seen.forEach((s, i) => ((s.at = films[i].currentTime), (s.moved = s.since = Date.now())));
    for (const v of running()) v.play().then(() => mine === turn && tell("playing"), (why) => refused(why, mine, v));
  }

  /** play() was turned down. Our own pause() also ends a play() that has not begun; that is no refusal. */
  function refused(why: { name?: string }, mine: number, v: HTMLVideoElement) {
    if (mine !== turn || stopped || !wanted || broken.size || why?.name !== "NotAllowedError") return;
    // Phones ask for a tap for each film. One that came after the tap does not stop those that play.
    const i = films.indexOf(v);
    if (loose && i >= 0 && !seen[i].told && seen.some((s) => s.told)) return fail(i);
    wanted = false;
    hold();
    enter("still");
    tell("blocked");
  }

  /** With patience: the others go on without this film. */
  function behind(i: number) {
    const s = seen[i];
    s.falls = Date.now() - s.since > CALM_MS ? 1 : s.falls + 1;
    s.late = true;
    s.aim = null;
    if (!films[i].paused) films[i].pause();
    films[i].playbackRate = 1;
  }

  /** With patience: a late film waits a little ahead of the others, and starts when they come by. */
  function chase(i: number, at: number) {
    const v = films[i];
    const s = seen[i];
    if (s.falls > MOST_FALLS) return fail(i);
    if (!hasEnough(v) && v.networkState !== NETWORK_EMPTY && ++s.quiet > DEAD_TICKS) return fail(i);
    if (!s.nudged && s.quiet * TICK_MS > nudgeAfter(v)) return nudge(v, s);
    if (v.readyState < HAVE_METADATA || v.seeking) return;
    if (!v.paused) v.pause(); // it was only nudged
    if (s.aim !== null && at < s.aim - LEAD_S / 8) return;
    if (s.aim !== null && at < s.aim + LEAD_S / 8 && hasEnough(v)) {
      s.late = false;
      s.at = v.currentTime;
      s.moved = s.since = Date.now();
      const mine = turn;
      return void v.play().catch((why) => refused(why, mine, v));
    }
    if (s.aim !== null) s.lead = Math.min(s.lead * 2, MAX_LEAD_S);
    // Near the end it is not worth it: at the start of the next round it comes back anyway.
    s.aim = at + s.lead < v.duration - LEAD_S ? at + s.lead : null;
    if (s.aim !== null) v.currentTime = s.aim;
  }

  function steer() {
    const now = Date.now();
    if (loose && !core().length) return films.length ? gather(last) : undefined;
    let left = running();
    if (!left.length) return again();
    const dry = left.filter((v) => {
      const s = seen[films.indexOf(v)];
      if (v.currentTime !== s.at) {
        s.at = v.currentTime;
        s.moved = now;
        if (!s.told) (s.told = true), s.inStep?.();
      }
      // Before the first frames are out, only a real lack of data counts.
      return v.readyState < HAVE_FUTURE_DATA || (now - s.since > SETTLE_MS && now - s.moved > STILL_MS);
    });
    if (dry.length && (!loose || dry.length === left.length)) return gather();
    if (loose) {
      const middle = median(left.map((v) => v.currentTime));
      const far = (v: HTMLVideoElement) => Math.abs(v.currentTime - middle) > FAR_S && now - seen[films.indexOf(v)].since > SETTLE_MS;
      left.forEach((v) => (dry.includes(v) || far(v)) && behind(films.indexOf(v)));
      left = running();
      if (!left.length) return gather(last);
      for (const v of [...films]) if (seen[films.indexOf(v)].late) chase(films.indexOf(v), middle);
    }
    const times = left.map((v) => v.currentTime);
    const middle = loose ? median(times) : times.reduce((a, b) => a + b, 0) / times.length;
    const apart = Math.max(...times) - Math.min(...times);
    if (!loose && apart > FAR_S && now - since > calmMs) {
      calmMs = Math.min(calmMs * 2, 10_000);
      return gather();
    }
    if (now - since > 10_000) calmMs = SETTLE_MS;
    left.forEach((v, i) => {
      const off = times[i] - middle;
      const rate = Math.abs(off) < CLOSE_S / 2 ? 1 : 1 - Math.max(-MAX_SPEED, Math.min(MAX_SPEED, off * GAIN));
      if (Math.abs(v.playbackRate - rate) > 0.004 || (rate === 1 && v.playbackRate !== 1)) v.playbackRate = rate;
    });
    last = where();
    onTime?.(last, length());
  }

  /** The last film has ended. */
  function again() {
    if (hidden()) return returned();
    onTime?.(length(), length());
    if (loop) return gather(0);
    wanted = false;
    hold();
    enter("still");
    tell("paused");
  }

  function fail(i: number) {
    if (stopped || broken.has(i)) return;
    if (loose && films.length > 1) {
      const { gone } = seen[i];
      leave(i);
      return gone?.();
    }
    if (loose) seen[i].gone?.();
    broken.add(i);
    hold();
    enter("still");
    // One more film is news, too.
    if (state === "failed") onChange?.(state);
    else tell("failed");
  }

  function tick() {
    if (stopped || broken.size) return;
    if (mode === "running") return hidden() ? returned() : steer();
    if (mode !== "gathering") return;
    check();
    if (mode !== "gathering" || hidden()) return;
    [...films].forEach((v) => {
      const i = films.indexOf(v);
      if (i < 0 || hasEnough(v)) return;
      const s = seen[i];
      // Without a source there is nothing to nudge or to give up on: it is still on its way to us.
      if (v.networkState === NETWORK_EMPTY) return void (s.quiet = 0);
      if (wanted && !s.nudged && Date.now() - since > nudgeAfter(v)) nudge(v, s);
      if (++s.quiet > DEAD_TICKS) fail(i);
    });
  }

  /** The films can be seen again, or no longer. */
  function returned() {
    // Nothing had to arrive in a hidden tab, and on a locked phone no timer ran.
    seen.forEach((s) => (s.quiet = 0));
    if (stopped || broken.size || !wanted) return;
    if (!hidden()) {
      if (mode !== "running") gather(mode === "gathering" ? goal : where());
    } else {
      if (mode === "running") {
        goal = where();
        enter("gathering");
      }
      hold(); // also a film that was nudged
    }
  }

  const unlisten: (() => void)[] = [];
  function on(target: EventTarget, name: string, act: () => void, off = unlisten) {
    target.addEventListener(name, act);
    off.push(() => target.removeEventListener(name, act));
  }
  function enlist(v: HTMLVideoElement, inStep?: () => void, gone?: () => void) {
    const now = Date.now();
    const s: Seen = { at: v.currentTime, moved: now, quiet: 0, nudged: false, placed: false, since: now, late: loose && mode !== "gathering", aim: null, lead: LEAD_S, falls: 0, told: false, inStep, gone, off: [] };
    films.push(v);
    seen.push(s);
    v.loop = false; // each film would go back on its own
    for (const name of ["loadedmetadata", "loadeddata", "canplay", "canplaythrough", "seeked", "progress"]) {
      on(v, name, () => {
        s.quiet = 0;
        check();
      }, s.off);
    }
    on(v, "waiting", () => !loose && mode === "running" && v.readyState < HAVE_FUTURE_DATA && !over(v) && gather(), s.off);
    on(v, "ended", () => mode === "running" && !running().length && core().length && again(), s.off);
    on(v, "error", () => fail(films.indexOf(v)), s.off);
    // Somebody else paused it: a headset, the system. Then all of them pause.
    on(v, "pause", () => mode === "running" && !s.late && !over(v) && v.paused && !hidden() && show.pause(), s.off);
    // So that the browser loads from there, and not the beginning first.
    if (loose) on(v, "loadedmetadata", () => mode === "gathering" && place(), s.off);
    if (v.error) queueMicrotask(() => films.includes(v) && fail(films.indexOf(v)));
  }
  function leave(i: number) {
    const [v] = films.splice(i, 1);
    seen.splice(i, 1)[0].off.forEach((off) => off());
    if (!v.paused) v.pause();
    check(); // the others may have waited for it
  }
  list.forEach((v) => enlist(v));
  if (typeof document !== "undefined") on(document, "visibilitychange", returned);
  if (typeof window !== "undefined") on(window, "pageshow", returned);
  const timer = setInterval(tick, TICK_MS);

  const show: Together = {
    play(from) {
      if (stopped || broken.size) return;
      wanted = true;
      const at = from ?? (running().length ? where() : 0);
      // Phones may load a film, and let it play later, only if play() is called during the tap.
      if (state !== "playing") films.forEach((v) => v.play().catch(() => {}));
      if (!everReady) tell("loading");
      gather(at);
    },
    pause() {
      if (stopped || broken.size) return;
      wanted = false;
      hold();
      if (everReady) enter("still");
      tell(everReady ? "paused" : "loading");
    },
    toggle() {
      if (state === "playing" || state === "waiting") show.pause();
      else show.play();
    },
    seek(to) {
      if (stopped || broken.size) return;
      gather(to);
    },
    get state() {
      return state;
    },
    get at() {
      return where();
    },
    get length() {
      return length();
    },
    get failed() {
      return [...broken];
    },
    fail,
    add: enlist,
    remove(v) {
      if (!stopped && films.includes(v)) leave(films.indexOf(v));
    },
    look: returned,
    stop() {
      if (stopped) return;
      hold();
      stopped = true;
      clearInterval(timer);
      [...unlisten, ...seen.flatMap((s) => s.off)].forEach((off) => off());
    },
  };
  queueMicrotask(check);
  return show;
}

function median(of: number[]): number {
  return [...of].sort((a, b) => a - b)[of.length >> 1];
}
