const VOTER_STORAGE_KEY = "realism_bench_voter_id";

// Without storage the ID lasts for this visit, so that two such visitors never share one.
let visit = "";

// getVoterID returns a stable anonymous per-browser voter ID so the server never repeats
// clips or A/B pairs you have already judged.
export function getVoterID(): string {
  try {
    const existing = window.localStorage.getItem(VOTER_STORAGE_KEY);
    if (existing && existing.length >= 8) return existing;
  } catch {
    // No storage.
  }
  return visit || newVoterID();
}

/** Replaces the ID. Later votes then belong to nobody who has voted before. */
export function newVoterID(): string {
  visit = `v_${Array.from(crypto.getRandomValues(new Uint8Array(8)), (b) => b.toString(16).padStart(2, "0")).join("")}`;
  try {
    window.localStorage.setItem(VOTER_STORAGE_KEY, visit);
  } catch {
    // It lasts for this visit.
  }
  return visit;
}
