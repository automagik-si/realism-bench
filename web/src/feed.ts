// One round of the voting feed: ten pairs, one vote on each. It knows nothing about the page.
import { ask, sendVote, type Sent } from "./ballot.ts";
import type { Kind, Outcome } from "./memory.ts";
import type { ArenaVoteResponse } from "./types.ts";

/**
 * So long must both films have played before an answer is sent. An earlier touch is not refused: it
 * waits, and can still be changed. docs/rfc-vote-feed.md, section 4, explains the number.
 */
export const LOOK_MS = 2000;
/** A vote that did not get through is sent again after these pauses. Then the visitor decides. */
const AGAIN_MS = [1000, 3000, 8000];

export interface FeedPair {
  pair_id: string;
  task: string;
  side_a: { video_url: string };
  side_b: { video_url: string };
  /** Both films are small enough to be loaded whole, and ahead of time. */
  light?: boolean;
}

export interface Round {
  kind: Kind;
  day?: string;
  /** Pairs of today's round that were judged before. */
  done: number;
  pairs: FeedPair[];
}

export interface Answer extends ArenaVoteResponse {
  /** Other people on these two films. The split is there only when they are enough. */
  others?: { people: number; a?: number; b?: number; same?: number };
}

export interface FeedState {
  phase: "loading" | "offline" | "empty" | "watch" | "sending" | "names" | "problem" | "end";
  round: Round | null;
  at: number;
  pair: FeedPair | null;
  /** The answer so far. While phase is "watch" it can be changed. */
  pick: Outcome | null;
  answer: Answer | null;
  problem: Exclude<Sent<Answer>["state"], "saved" | "gone" | "already"> | null;
  /** What became of each pair, in order. */
  marks: ("" | "voted" | "skipped")[];
  /** Why this pair came without the visitor asking for it: the server had forgotten the round, or the last pair was judged before. */
  note: "" | "renewed" | "already";
}

export interface FeedOptions {
  voter: () => string;
  layout: () => "stacked" | "side";
  show: (s: FeedState) => void;
  /** Called once for every vote that the server has stored. */
  saved: (pair: FeedPair, pick: Outcome, answer: Answer, round: Round) => void;
  /** Called when a round has no pairs for this visitor. */
  empty?: (round: Round) => void;
  /** Called once when the last pair is behind us, unless no pair got a vote. */
  finished: (round: Round) => void;
  wait?: (ms: number) => Promise<void>;
}

const START: FeedState = { phase: "loading", round: null, at: 0, pair: null, pick: null, answer: null, problem: null, marks: [], note: "" };

export function startFeed({ voter, layout, show, saved, empty, finished, wait = (ms) => new Promise((r) => setTimeout(r, ms)) }: FeedOptions) {
  let state = START;
  let turn = 0; // answers that belong to an earlier pair or round are ignored
  let looked = 0;
  let key = "";
  let owner = "";
  let wish: { kind: Kind; task: string } = { kind: "free", task: "" };
  const set = (change: Partial<FeedState>) => show((state = { ...state, ...change }));

  function begin(kind: Kind, task = "", renewed = false) {
    const note = renewed ? "renewed" : "";
    const mine = ++turn;
    wish = { kind, task };
    owner = voter();
    set({ ...START, note });
    const query = new URLSearchParams({ kind, voter: owner, ...(task && { task }) });
    ask<Round>(`/api/v1/arena/round?${query}`).then(
      (round) => {
        if (mine !== turn) return;
        if (!round.pairs.length) {
          empty?.(round);
          return void (mine === turn && set({ phase: "empty", round }));
        }
        open(round, 0, round.pairs.map(() => ""), note);
      },
      () => mine === turn && set({ phase: "offline" }),
    );
  }

  function open(round: Round, at: number, marks: FeedState["marks"], note: FeedState["note"] = "") {
    turn++;
    looked = 0;
    key = "";
    set({ phase: "watch", round, at, pair: round.pairs[at], pick: null, answer: null, problem: null, marks, note });
  }

  /** Both films have played for this many more milliseconds. */
  function look(ms: number) {
    if (state.phase !== "watch") return;
    looked += ms;
    if (state.pick && looked >= LOOK_MS) void send();
  }

  /** An answer about the pair with this ID. */
  function pick(id: string, o: Outcome) {
    if (state.phase !== "watch" || state.pair?.pair_id !== id) return;
    if (o !== state.pick) set({ pick: o });
    if (looked >= LOOK_MS) void send();
  }

  async function send() {
    const { pair, pick, round, at } = state;
    if (!pair || !pick || !round) return;
    const mine = ++turn;
    // The key stays the same when the vote is sent again. The server then stores it once and
    // repeats its answer.
    key ||= Array.from(crypto.getRandomValues(new Uint8Array(8)), (b) => b.toString(16).padStart(2, "0")).join("");
    const who = voter();
    const body = { pair_id: pair.pair_id, outcome: pick, voter: who, vote_key: key, layout: layout(), watch_ms: Math.round(looked) };
    set({ phase: "sending", problem: null });
    for (let tries = 0; ; tries++) {
      const sent = await sendVote<Answer>("/api/v1/arena/vote", body);
      if (sent.state === "saved") {
        // Whoever has forgotten everything in the meantime is somebody else.
        if (who !== voter()) return;
        // The vote is stored, also when the visitor has moved on in the meantime.
        saved(pair, pick, sent.answer, round);
        if (mine === turn) set({ phase: "names", answer: sent.answer, marks: marked(state.marks, at, "voted") });
        return;
      }
      if (mine !== turn) return;
      if (sent.state === "gone") return begin(wish.kind, wish.task, true);
      // Judged before, in another tab or on another page. There is nothing to decide, so go on.
      if (sent.state === "already") return go("skipped", "already");
      if (sent.state !== "failed" || tries >= AGAIN_MS.length) return set({ phase: "problem", problem: sent.state });
      await wait(AGAIN_MS[tries]);
      if (mine !== turn) return;
    }
  }

  /** On from the pair with this ID to the next one. Before the vote this leaves the pair out. If the pair is no longer open, nothing happens. */
  function next(id: string) {
    const { pair, phase } = state;
    if (pair?.pair_id !== id || (phase !== "names" && phase !== "problem" && phase !== "watch")) return;
    go(phase === "names" ? "voted" : "skipped");
  }

  function go(as: "voted" | "skipped", note: FeedState["note"] = "") {
    const { round, at, marks } = state;
    if (!round) return;
    const now = marked(marks, at, as);
    if (at + 1 < round.pairs.length) return open(round, at + 1, now, note);
    turn++;
    set({ phase: "end", pair: null, marks: now, note });
    // Whoever has forgotten everything in the meantime has not played this round.
    if (now.includes("voted") && owner === voter()) finished(round);
  }

  return {
    begin,
    pick,
    look,
    next,
    retry: () => (state.phase === "problem" ? void send() : state.phase === "offline" ? begin(wish.kind, wish.task) : undefined),
    /** The server no longer has this round. */
    renew: () => begin(wish.kind, wish.task, true),
    stop: () => void turn++,
  };
}

function marked(marks: FeedState["marks"], at: number, as: "voted" | "skipped"): FeedState["marks"] {
  return marks.map((m, i) => (i === at ? as : m));
}

export type Feed = ReturnType<typeof startFeed>;
