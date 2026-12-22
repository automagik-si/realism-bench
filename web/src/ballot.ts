// Asks for something to vote on and sends the vote. The server decides what counts as a vote.
import { useCallback, useEffect, useRef, useState } from "react";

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

async function ask<I>(url: string): Promise<I> {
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
  vote: (body: object) => void;
  retry: () => void;
}

/** One item at a time, and one vote on each. */
export function useBallot<I extends { available: boolean }, R>(nextURL: string, voteURL: string): Ballot<I, R> {
  type State = Pick<Ballot<I, R>, "phase" | "item" | "answer" | "problem">;
  const [state, setState] = useState<State>({ phase: "loading", item: null, answer: null, problem: null });
  const turn = useRef(0);
  const open = useRef(false);
  const body = useRef<object | null>(null);

  const next = useCallback(
    (repeats = false) => {
      const mine = ++turn.current;
      open.current = false;
      body.current = null;
      setState({ phase: "loading", item: null, answer: null, problem: null });
      ask<I>(nextURL + (repeats ? "&allow_repeats=1" : "")).then(
        (item) => {
          if (mine !== turn.current) return;
          open.current = item.available;
          setState({ phase: item.available ? "open" : "none", item, answer: null, problem: null });
        },
        () => mine === turn.current && setState({ phase: "offline", item: null, answer: null, problem: null }),
      );
    },
    [nextURL],
  );

  useEffect(() => {
    next();
    return () => {
      turn.current++;
    };
  }, [next]);

  const send = useCallback(() => {
    const mine = turn.current;
    setState((s) => ({ ...s, phase: "saving", problem: null }));
    void sendVote<R>(voteURL, body.current ?? {}).then((sent) => {
      if (mine !== turn.current) return;
      if (sent.state === "saved") setState((s) => ({ ...s, phase: "done", answer: sent.answer }));
      else setState((s) => ({ ...s, phase: "problem", problem: sent.state }));
    });
  }, [voteURL]);

  const vote = useCallback(
    (b: object) => {
      if (!open.current) return;
      open.current = false;
      body.current = b;
      send();
    },
    [send],
  );

  return { ...state, next, vote, retry: send };
}

/** Voting opens once 40% of the film or three seconds of it have been watched. */
export function watchedEnough(at: number, length: number): boolean {
  return length > 0 && (at >= 3 || at / length >= 0.4);
}
