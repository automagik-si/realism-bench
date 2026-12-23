const KEY = "realism_bench_voter_id";

// The ID of this visit, and what the storage held when this page last looked. As long as that is the
// same, the ID of the visit counts: a browser may refuse to store or to delete, and a new ID must not
// give way to an old one. When it has changed, another tab knows better.
let visit = "";
let seen: string | null | undefined;

function stored(): string | null | undefined {
  try {
    return window.localStorage.getItem(KEY);
  } catch {
    return undefined; // no storage
  }
}

// getVoterID returns a stable anonymous per-browser voter ID so the server never repeats
// clips or A/B pairs you have already judged.
export function getVoterID(): string {
  const now = stored();
  if (visit && now === seen) return visit;
  seen = now;
  return now && now.length >= 8 ? (visit = now) : newVoterID();
}

/** Replaces the ID. Later votes then belong to nobody who has voted before. */
export function newVoterID(): string {
  visit = `v_${Array.from(crypto.getRandomValues(new Uint8Array(8)), (b) => b.toString(16).padStart(2, "0")).join("")}`;
  try {
    // First out with the old one: a full storage refuses the new one, but not this.
    window.localStorage.removeItem(KEY);
    window.localStorage.setItem(KEY, visit);
  } catch {
    // It lasts for this visit.
  }
  seen = stored();
  return visit;
}
