export const VOTER_STORAGE_KEY = "realism_bench_voter_id";

// The ID of this visit. Once there is one it counts, whatever the storage says: a browser may refuse
// to store or to delete, and a new ID must not give way to an old one.
let visit = "";

// getVoterID returns a stable anonymous per-browser voter ID so the server never repeats
// clips or A/B pairs you have already judged.
export function getVoterID(): string {
  if (visit) return visit;
  try {
    const existing = window.localStorage.getItem(VOTER_STORAGE_KEY);
    if (existing && existing.length >= 8) return (visit = existing);
  } catch {
    // No storage.
  }
  return newVoterID();
}

/** The next question for the ID looks into the storage again. */
export function rereadVoterID(): void {
  visit = "";
}

/** Replaces the ID. Later votes then belong to nobody who has voted before. */
export function newVoterID(): string {
  visit = `v_${Array.from(crypto.getRandomValues(new Uint8Array(8)), (b) => b.toString(16).padStart(2, "0")).join("")}`;
  try {
    // First out with the old one: a full storage refuses the new one, but not this.
    window.localStorage.removeItem(VOTER_STORAGE_KEY);
    window.localStorage.setItem(VOTER_STORAGE_KEY, visit);
  } catch {
    // It lasts for this visit.
  }
  return visit;
}
