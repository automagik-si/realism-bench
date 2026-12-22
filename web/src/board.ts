import { useEffect, useRef, useState } from "react";
import type { LeaderboardResponse } from "./types";

export interface Filters {
  task: string;
  allSetups: boolean;
  unfinished: boolean;
  realtime: boolean;
  batch: boolean;
}

export const NO_FILTERS: Filters = { task: "", allSetups: false, unfinished: false, realtime: false, batch: false };

export function boardURL(f: Filters, cutoff: string): string {
  const q = new URLSearchParams({ suite: "2.0" });
  if (f.task) q.set("task", f.task);
  if (!f.allSetups) q.set("best_per_model", "1");
  if (!f.unfinished) q.set("complete", "1");
  if (f.realtime) q.set("realtime", "1");
  if (f.batch) q.set("batch_only", "1");
  if (cutoff) q.set("vote_cutoff", cutoff);
  return `/api/v1/leaderboard?${q}`;
}

// Kept while the page is open, so that going back from a run shows the list at once.
const seen = new Map<string, LeaderboardResponse>();
const asked = new Map<string, Promise<LeaderboardResponse>>();
let pinned = "";

/** The wall and the list ask for the same thing at the start; they share one request. */
function load(key: string, url: string): Promise<LeaderboardResponse> {
  const running = asked.get(key);
  if (running) return running;
  const request = fetch(url)
    .then(async (r) => {
      if (!r.ok) throw new Error(String(r.status));
      const data = (await r.json()) as LeaderboardResponse;
      seen.set(key, data);
      return data;
    })
    .finally(() => asked.delete(key));
  asked.set(key, request);
  return request;
}

export interface Board {
  data: LeaderboardResponse | null;
  failed: boolean;
  loading: boolean;
  /** Votes are counted up to this instant, in every request of this visit. */
  cutoff: string;
  reload: () => void;
}

/**
 * Loads the list. The first answer fixes the vote cutoff for the whole visit, so that changing a
 * filter never mixes two states of the votes; reload asks for a new one.
 */
export function useBoard(filters: Filters, askedCutoff = ""): Board {
  const [cutoff, setCutoff] = useState(askedCutoff || pinned);
  const [round, setRound] = useState(0);
  const key = `${JSON.stringify(filters)}|${askedCutoff}`;
  const [state, setState] = useState<{ key: string; data: LeaderboardResponse | null; failed: boolean }>(() => ({
    key,
    data: seen.get(key) ?? null,
    failed: false,
  }));
  const cutoffRef = useRef(cutoff);
  cutoffRef.current = askedCutoff || cutoff;

  useEffect(() => {
    const known = seen.get(key);
    if (known) {
      setState({ key, data: known, failed: false });
      return;
    }
    let stale = false;
    load(key, boardURL(JSON.parse(key.slice(0, key.lastIndexOf("|"))), cutoffRef.current))
      .then((data) => {
        if (stale) return;
        if (!cutoffRef.current && data.vote_cutoff_at) {
          pinned = data.vote_cutoff_at;
          setCutoff(pinned);
        }
        setState({ key, data, failed: false });
      })
      .catch(() => {
        if (!stale) setState((old) => ({ key, data: old.data, failed: true }));
      });
    return () => {
      stale = true;
    };
  }, [key, round]);

  return {
    data: state.data,
    failed: state.failed && state.key === key,
    loading: state.key !== key,
    cutoff: askedCutoff || cutoff,
    reload: () => {
      seen.clear();
      pinned = "";
      cutoffRef.current = askedCutoff;
      setCutoff(askedCutoff);
      setRound((n) => n + 1);
    },
  };
}
