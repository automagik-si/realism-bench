// Resting the mouse on the wall plays all pictures in step, and leaving it brings back the moment from
// before. The address of the page stays as it was, because the visitor has chosen nothing.
import type { Moment } from "./components/MomentPicker";

export const REST_MS = 350;

/** The visitor's browser asks for less data. */
export function savesData(): boolean {
  return Boolean((globalThis.navigator as { connection?: { saveData?: boolean } } | undefined)?.connection?.saveData);
}

export interface Actions {
  /** The moment that the controls show now. */
  moment: Moment;
  /** The one after it. */
  next: Moment;
  playing: boolean;
  go: (m: Moment) => void;
  setPlaying: (on: boolean) => void;
}

/** now gives the actions of the latest render, so that nothing old is used after the wait. */
export function hoverPlay(now: () => Actions) {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let back: Moment | null = null;
  return {
    /** Whether the pictures play only because the mouse rests on them. */
    get on() {
      return back !== null;
    },
    enter() {
      clearTimeout(timer);
      if (now().playing) return;
      timer = setTimeout(() => {
        const { moment, next, go, setPlaying } = now();
        back = moment;
        go(next);
        setPlaying(true);
      }, REST_MS);
    },
    leave() {
      clearTimeout(timer);
      if (!back) return;
      now().setPlaying(false);
      now().go(back);
      back = null;
    },
    /** The visitor has used the controls. What they chose stays, also when the mouse leaves. */
    stop() {
      clearTimeout(timer);
      back = null;
    },
  };
}
