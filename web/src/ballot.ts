// Asks for something to vote on and sends the vote. The server decides what counts as a vote.
import { useEffect, useMemo, useState } from "react";
import { dropFilm, preloadFilms } from "./filmLoads.ts";

const LIMIT_MS = 20_000;

/** What became of a vote. Only "failed" can be sent again. */
export type Sent<R> =
  | { state: "saved"; answer: R }
  | { state: "already" } // an earlier try arrived, or this person has voted on it before
  | { state: "gone" } // the server forgets what it handed out after two hours, or when it restarts
  | { state: "signin" }
  | { state: "failed" };

export async function sendVote<R>(url: string, body: object): Promise<Sent<R>> {
  try {
    const r = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(LIMIT_MS),
    });
    if (r.ok) return { state: "saved", answer: (await r.json()) as R };
    if (r.status === 409) return { state: "already" };
    if (r.status === 404) return { state: "gone" };
    if (r.status === 401) return { state: "signin" };
  } catch {
    // No connection, no answer in time, or an answer that cannot be read. The vote may have been
    // saved; sending the same one again then answers "already".
  }
  return { state: "failed" };
}

export async function ask<I>(url: string): Promise<I> {
  const r = await fetch(url, { signal: AbortSignal.timeout(LIMIT_MS) });
  if (!r.ok) throw new Error(String(r.status));
  return (await r.json()) as I;
}

type Phase = "loading" | "offline" | "none" | "open" | "saving" | "done" | "problem";

export interface Ballot<I, R> {
  phase: Phase;
  item: I | null;
  answer: R | null;
  problem: Exclude<Sent<R>["state"], "saved"> | null;
  /** Loads the next item. Its argument allows items that this person has already voted on. */
  next: (repeats?: boolean) => void;
  /** Loads the next item now, while this one is still open. next() then shows it at once. */
  prepare: () => void;
  vote: (body: object) => void;
  retry: () => void;
}

/** What prepare() needs to know about an item. */
export interface Ahead<I> {
  id: (item: I) => string | undefined;
  /** The films to load, and to drop when the item is not shown after all. */
  films: (item: I) => string[];
}
interface Item {
  available: boolean;
  judged_by_voter?: number;
}

interface Prepared<I> {
  item: Promise<I | null>;
  at: number;
  dropped: boolean;
}

/** The server forgets what it handed out after two hours. */
const STALE_MS = 3_600_000;

type State<I, R> = Pick<Ballot<I, R>, "phase" | "item" | "answer" | "problem">;
const LOADING = { phase: "loading", item: null, answer: null, problem: null } as const;

/** One item at a time, and one vote on each. show gets every new state. */
export function startBallot<I extends Item, R>(nextURL: string, voteURL: string, show: (s: State<I, R>) => void, ahead?: Ahead<I>) {
  let turn = 0;
  let state: State<I, R> = LOADING;
  const set = (change: Partial<State<I, R>>) => show((state = { ...state, ...change }));
  let open = false;
  // The vote that may be sent. While it is on its way, and once the server has it, there is none.
  let ready: object | null = null;
  let prepared: Prepared<I> | null = null;
  // The prepared item that next() waits for.
  let coming: Prepared<I> | null = null;

  function prepare() {
    const id = state.item?.available && ahead?.id(state.item);
    if (!ahead || !id || prepared) return;
    const mine: Prepared<I> = { at: Date.now(), dropped: false, item: Promise.resolve(null) };
    prepared = mine;
    mine.item = ask<I>(`${nextURL}&after=${encodeURIComponent(id)}`).then(
      (item) => {
        // "Nothing left" is not certain while this item is open: it may be skipped.
        if (!item.available || mine.dropped) return null;
        preloadFilms(ahead.films(item));
        return item;
      },
      () => null,
    );
  }

  /** A prepared item that nobody will see: its films need not load, or stay. */
  function letGo(one: Prepared<I> | null) {
    if (!one) return;
    one.dropped = true;
    void one.item.then((item) => item && ahead?.films(item).forEach(dropFilm));
  }

  function next(repeats = false) {
    const mine = ++turn;
    letGo(coming);
    const unfit = prepared && (repeats || Date.now() - prepared.at >= STALE_MS);
    if (unfit) letGo(prepared);
    coming = unfit ? null : prepared;
    prepared = null;
    const voted = state.phase === "done" ? 1 : 0; // the server did not know of this vote yet
    const early = coming?.item.then((item) => item && { ...item, judged_by_voter: (item.judged_by_voter ?? 0) + voted });
    open = false;
    ready = null;
    set(LOADING);
    const fresh = () => ask<I>(nextURL + (repeats ? "&allow_repeats=1" : ""));
    (early ? early.then((item) => item ?? fresh()) : fresh()).then(
      (item) => {
        if (mine !== turn) return;
        coming = null; // from here on the page has it
        open = item.available;
        set({ phase: open ? "open" : "none", item });
      },
      () => mine === turn && set({ phase: "offline" }),
    );
  }

  function retry() {
    if (!ready) return;
    const [mine, body] = [turn, ready];
    ready = null;
    set({ phase: "saving", problem: null });
    void sendVote<R>(voteURL, body).then((sent) => {
      if (mine !== turn) return;
      if (sent.state === "failed") ready = body;
      if (sent.state === "saved") set({ phase: "done", answer: sent.answer });
      else set({ phase: "problem", problem: sent.state });
    });
  }

  function vote(body: object) {
    if (!open) return;
    open = false;
    ready = body;
    retry();
  }

  /** Answers that are still on their way are ignored from here on. */
  function stop() {
    turn++;
    open = false;
    ready = null;
    letGo(coming);
    letGo(prepared);
    coming = prepared = null;
  }

  return { next, prepare, vote, retry, stop };
}

/** Keep "ahead" outside the component: a new one starts a new ballot. */
export function useBallot<I extends Item, R>(nextURL: string, voteURL: string, ahead?: Ahead<I>): Ballot<I, R> {
  const [state, setState] = useState<State<I, R>>(LOADING);
  const { next, prepare, vote, retry, stop } = useMemo(() => startBallot<I, R>(nextURL, voteURL, setState, ahead), [nextURL, voteURL, ahead]);
  useEffect(() => {
    next();
    return stop;
  }, [next, stop]);
  return { ...state, next, prepare, vote, retry };
}

/** Voting opens once 40% of the film or three seconds of it have been watched. */
export function watchedEnough(at: number, length: number): boolean {
  return length > 0 && (at >= 3 || at / length >= 0.4);
}
