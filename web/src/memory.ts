// What the voting feed remembers. It stays on this device; "Forget everything" deletes it.
import { newVoterID } from "./voter.ts";

export type Outcome = "A" | "B" | "tie";
export type Kind = "free" | "daily" | "close" | "versions";

export interface Vote {
  /** When, in seconds. */
  t: number;
  kind: Kind;
  scene: string;
  /** The runs that made the two films, and the names of their models. */
  a: string;
  b: string;
  ma: string;
  mb: string;
  o: Outcome;
}

export interface Memory {
  votes: Vote[];
  /** Rounds played to the end. */
  rounds: number;
  /** The days with a finished round, by the visitor's calendar: 2026-12-22. */
  days: string[];
  /** The last daily round that was finished, by the server's calendar. */
  daily: string;
}

const KEY = "rb_feed";
/** Older votes make room. A visitor needs months to get here. */
const MOST_VOTES = 2000;
const MOST_DAYS = 400;
const EMPTY: Memory = { votes: [], rounds: 0, days: [], daily: "" };

const isDay = (d: unknown): d is string => typeof d === "string" && /^\d{4}-\d\d-\d\d$/.test(d);
const isVote = (v: unknown): v is Vote => {
  const x = v as Vote;
  return Boolean(x) && ["a", "b", "ma", "mb", "scene", "kind"].every((k) => typeof x[k as keyof Vote] === "string") && ["A", "B", "tie"].includes(x.o) && Number.isFinite(x.t);
};

/** Reads what an earlier visit stored. Anything that cannot be read counts as nothing. */
export function remember(): Memory {
  try {
    const m = JSON.parse(window.localStorage.getItem(KEY) ?? "{}") as Partial<Memory>;
    return {
      votes: Array.isArray(m.votes) ? m.votes.filter(isVote) : [],
      rounds: Number.isInteger(m.rounds) && m.rounds! > 0 ? m.rounds! : 0,
      days: Array.isArray(m.days) ? m.days.filter(isDay) : [],
      daily: isDay(m.daily) ? m.daily : "",
    };
  } catch {
    return EMPTY;
  }
}

/** Stores it. False when the browser refuses: storage is blocked or full. */
export function keep(m: Memory): boolean {
  try {
    window.localStorage.setItem(KEY, JSON.stringify(m));
    return true;
  } catch {
    return false;
  }
}

/** Deletes everything, also the random voter ID, so that later votes cannot be joined to earlier ones. */
export function forget(): Memory {
  try {
    window.localStorage.removeItem(KEY);
  } catch {
    // Then nothing was stored.
  }
  newVoterID();
  return EMPTY;
}

export function withVote(m: Memory, v: Vote): Memory {
  return { ...m, votes: [...m.votes, v].slice(-MOST_VOTES) };
}

export function withRound(m: Memory, today: string, daily = ""): Memory {
  const days = m.days.includes(today) ? m.days : [...m.days, today].sort().slice(-MOST_DAYS);
  return { ...m, rounds: m.rounds + 1, days, daily: daily || m.daily };
}

/** The visitor's own date. */
export function dayOf(d: Date): string {
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

/** Days played without a gap of more than one day off. 0 when the last one is too long ago. */
export function streak(days: string[], today: string): number {
  const at = (d: string) => Date.parse(`${d}T00:00:00Z`) / 86_400_000;
  let from = at(today);
  let count = 0;
  for (const d of [...days].sort().reverse()) {
    const gap = from - at(d);
    if (gap < 0) continue; // the clock was wrong once
    if (gap > 2) break;
    count++;
    from = at(d);
  }
  return count;
}

/** The rounds that open one after the other. Only finished rounds count, never an answer. */
export const OPENS: { kind: "scene" | "close" | "versions"; after: number; name: string; note: string }[] = [
  { kind: "scene", after: 1, name: "One scene", note: "Ten pairs of the scene you like most" },
  { kind: "close", after: 2, name: "Nearly equal", note: "Films that the AI judges scored almost the same" },
  { kind: "versions", after: 3, name: "Same model, other version", note: "For example 4-bit against 16-bit. Can you see it?" },
];
