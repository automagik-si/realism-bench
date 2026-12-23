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

/** An address can ask for the votes up to an instant. That holds for as long as the address does, and never for the visit. */
export function boardRequest(f: Filters, askedCutoff: string): { key: string; url: string } {
  return { key: `${JSON.stringify(f)}|${askedCutoff}`, url: boardURL(f, askedCutoff || pinned) };
}

/** The first answer without such a wish fixes the votes for the whole visit. */
export function pin(askedCutoff: string, data: Pick<LeaderboardResponse, "vote_cutoff_at">) {
  if (!askedCutoff && !pinned) pinned = data.vote_cutoff_at ?? "";
}

/** The wall and the list ask for the same thing at the start; they share one request. */
export function load(key: string, url: string): Promise<LeaderboardResponse> {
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
  /** The votes in these data are counted up to this instant. */
  cutoff: string;
  reload: () => void;
}

/**
 * Loads the list. The first answer fixes the vote cutoff for the whole visit, so that changing a
 * filter never mixes two states of the votes; reload asks for a new one.
 */
export function useBoard(filters: Filters, askedCutoff = ""): Board {
  const [round, setRound] = useState(0);
  const { key, url } = boardRequest(filters, askedCutoff);
  const [state, setState] = useState<{ key: string; data: LeaderboardResponse | null; failed: boolean }>(() => ({
    key,
    data: seen.get(key) ?? null,
    failed: false,
  }));
  const latest = useRef(url);
  latest.current = url;

  useEffect(() => {
    const known = seen.get(key);
    if (known) {
      setState({ key, data: known, failed: false });
      return;
    }
    let stale = false;
    load(key, latest.current)
      .then((data) => {
        if (stale) return;
        pin(askedCutoff, data);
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
    cutoff: askedCutoff || state.data?.vote_cutoff_at || pinned,
    reload: () => {
      seen.clear();
      pinned = "";
      latest.current = boardURL(filters, askedCutoff);
      setRound((n) => n + 1);
    },
  };
}
