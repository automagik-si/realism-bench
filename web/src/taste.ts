// What a visitor's own votes say about which models they like. docs/rfc-vote-feed.md, section 5,
// explains the method: Bradley-Terry strengths with a normal prior, and how sure they are.

/** One answer about two different models: 1 when a was better, 0.5 for "about the same". */
export interface Game {
  a: string;
  b: string;
  won: 0 | 0.5 | 1;
}

/** Fewer answers than this never name a favourite. */
export const ENOUGH = 10;
/**
 * So sure must it be that a model is the visitor's first, before the site calls it the favourite. The
 * page looks after every vote, so chance gets many tries, and the fewer models there are the easier
 * one of them leads. The server also asks most about the leading models, which gives chance more
 * tries. With these numbers fewer than 1 in 20 visitors who answer by coin toss are ever told of a
 * favourite within 100 votes. tests/feed.test.mjs counts them for 2 to 12 models.
 */
export const needed = (models: number) => 1 - Math.min(0.035, 0.0025 * (models - 1) ** 2);
/** The same for one sentence about any two models: there are many pairs, and one of them leads by chance. */
const SURE_OF_A_PAIR = 0.9997;
/** The models in the running hold the visitor's first with this certainty. */
const GROUP = 0.9;
/** AI judges disagree with a visitor only about films that they scored this far apart. */
export const JUDGES_APART = 5;

/* Names */

// The parts of a name that say how a model is stored or served, not what it is.
// internal/server/round.go has the same list, and both are tested on the same names.
const FORMAT = /^(fp\d+|bf16|int[48]|nvfp4|nf4|awq|gptq|gguf|mlx|ud|q\d+|iq\d+|k|m|s|xl|xxs|xs|dflash\d*|dspark|mtp\d*)$/;
const EFFORTS = ["low", "medium", "high", "xhigh", "max"];

/** A model name without its owner, effort and format. */
export function plainName(model: string): string {
  const words = model.trim().toLowerCase().split("/").pop()!.split(/[-_]+/).filter(Boolean);
  const kept = words.filter((w, i) => i === 0 || !FORMAT.test(w));
  if (kept.length > 2 && EFFORTS.includes(kept[kept.length - 1])) kept.pop();
  return kept.join("-");
}

/**
 * Maps each model name to its base model: the shortest other name that it contains. A version of a
 * model counts as that model.
 */
export function baseModels(models: string[]): Map<string, string> {
  const names = [...new Set(models.map(plainName))];
  const inside = names.filter((n) => n.includes("-"));
  return new Map(
    models.map((m) => {
      const name = plainName(m);
      const bases = inside.filter((o) => `-${name}-`.includes(`-${o}-`)).sort((x, y) => x.length - y.length || (x < y ? -1 : 1));
      return [m, bases[0] ?? name];
    }),
  );
}

/* Strengths */

const chance = (d: number) => 1 / (1 + Math.exp(-d));

export interface Taste {
  models: string[];
  mean: number[];
  cov: number[][];
  /** How many answers each model appears in. */
  met: number[];
  games: number;
}

/**
 * The most likely strengths with their uncertainty. start gives the strengths to begin with, 0 for
 * a model without one; every one of them is uncertain by 1.
 */
export function fit(models: string[], games: Game[], start: Record<string, number> = {}): Taste {
  const n = models.length;
  const at = new Map(models.map((m, i) => [m, i]));
  const known = games.flatMap((g) => {
    const [i, j] = [at.get(g.a), at.get(g.b)];
    return i === undefined || j === undefined || i === j ? [] : [{ i, j, won: g.won }];
  });
  const begin = models.map((m) => start[m] ?? 0);
  const mean = [...begin];
  let cov: number[][] = [];
  const met = models.map(() => 0);
  for (const g of known) {
    met[g.i]++;
    met[g.j]++;
  }
  for (let round = 0; round < 25; round++) {
    cov = models.map((_, i) => models.map((_, j) => (i === j ? 1 : 0)));
    const pull = mean.map((m, i) => begin[i] - m);
    for (const g of known) {
      const p = chance(mean[g.i] - mean[g.j]);
      pull[g.i] += g.won - p;
      pull[g.j] -= g.won - p;
      learn(cov, g.i, g.j, p * (1 - p));
    }
    let largest = 0;
    for (let i = 0; i < n; i++) {
      const step = cov[i].reduce((sum, c, j) => sum + c * pull[j], 0);
      mean[i] += step;
      largest = Math.max(largest, Math.abs(step));
    }
    if (largest < 1e-6) break;
  }
  return { models, mean, cov, met, games: known.length };
}

/** One more answer with this much information. (Sherman-Morrison: no matrix has to be inverted.) */
function learn(cov: number[][], i: number, j: number, info: number) {
  const k = info / (1 + info * spread(cov, i, j));
  const d = cov.map((row) => row[i] - row[j]);
  for (let x = 0; x < d.length; x++) for (let y = 0; y < d.length; y++) cov[x][y] -= k * d[x] * d[y];
}

/** The variance of the difference between two strengths. */
const spread = (cov: number[][], i: number, j: number) => cov[i][i] + cov[j][j] - 2 * cov[i][j];

/** How likely it is that the visitor likes model i more than model j. */
export function prefers(t: Taste, i: number, j: number): number {
  return normal((t.mean[i] - t.mean[j]) / Math.sqrt(spread(t.cov, i, j) || 1));
}

/** The normal distribution up to z (Zelen and Severo, right to 7 digits). */
function normal(z: number): number {
  const t = 1 / (1 + 0.2316419 * Math.abs(z));
  const tail = ((Math.exp((-z * z) / 2) * t) / Math.sqrt(2 * Math.PI)) * (0.31938153 + t * (-0.356563782 + t * (1.781477937 + t * (-1.821255978 + t * 1.330274429))));
  return z > 0 ? 1 - tail : tail;
}

/** How much of what could be known about the visitor's taste is known: 0 before the first vote, towards 1. */
export function focus(t: Taste): number {
  let sum = 0;
  let pairs = 0;
  for (let i = 0; i < t.models.length; i++) for (let j = 0; j < i; j++, pairs++) sum += spread(t.cov, i, j) / 2;
  return pairs ? 1 - sum / pairs : 0;
}

const DRAWS = 4000;

/** How likely each of the given models is the first among them. Always the same for the same votes. */
export function chancesToBeFirst(t: Taste, among: number[]): number[] {
  const n = among.length;
  if (!n) return [];
  const root = cholesky(among.map((i) => among.map((j) => t.cov[i][j])));
  const random = randomFrom(n * 7919 + t.games);
  const wins = among.map(() => 0);
  const z = new Array<number>(n);
  for (let d = 0; d < DRAWS; d++) {
    let best = 0;
    let top = -Infinity;
    for (let i = 0; i < n; i++) {
      z[i] = Math.sqrt(-2 * Math.log(1 - random())) * Math.cos(2 * Math.PI * random());
      let v = t.mean[among[i]];
      for (let j = 0; j <= i; j++) v += root[i][j] * z[j];
      if (v > top) [top, best] = [v, i];
    }
    wins[best]++;
  }
  return wins.map((w) => w / DRAWS);
}

function cholesky(m: number[][]): number[][] {
  const root = m.map((row) => row.map(() => 0));
  for (let i = 0; i < m.length; i++) {
    for (let j = 0; j <= i; j++) {
      let sum = m[i][j];
      for (let k = 0; k < j; k++) sum -= root[i][k] * root[j][k];
      root[i][j] = i === j ? Math.sqrt(Math.max(sum, 1e-12)) : sum / root[j][j];
    }
  }
  return root;
}

/** Mulberry32: a small random generator that starts from a number. */
function randomFrom(seed: number): () => number {
  let s = seed >>> 0;
  return () => {
    s = (s + 0x6d2b79f5) >>> 0;
    let t = Math.imul(s ^ (s >>> 15), 1 | s);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/* The profile */

export interface Place {
  model: string;
  /** Answers with this model. */
  met: number;
  /** How likely it is the visitor's first. */
  first: number;
}

export interface Profile {
  /** The models that the visitor has met, the liked ones first. */
  places: Place[];
  /** The models that can still be the visitor's first, the likeliest first: see IN_THE_RUNNING. */
  running: string[];
  /** The first place, once it is certain enough. Then it is the only one in the running. */
  favourite: Place | null;
  focus: number;
  games: number;
  taste: Taste;
}

/**
 * A model is ruled out when it is not needed for a group that holds the first with 90% certainty, and its own
 * chance is less than a third of an equal share. Without the second part one of eleven models would be "out"
 * before the first vote.
 */
const IN_THE_RUNNING = 1 / 3;

export function profile(models: string[], games: Game[], start: Record<string, number> = {}): Profile {
  const taste = fit(models, games, start);
  const firsts = chancesToBeFirst(taste, models.map((_, i) => i));
  const all = models.map((model, i) => ({ model, met: taste.met[i], first: firsts[i], mean: taste.mean[i] }));
  // One order for everything: the most likely strengths. A model without votes has 0, the average.
  const places = all
    .filter((m) => m.met > 0)
    .sort((x, y) => y.mean - x.mean || y.met - x.met || (x.model < y.model ? -1 : 1))
    .map(({ mean: _, ...place }) => place);
  const favourite = taste.games >= ENOUGH && models.length > 1 && places[0]?.first >= needed(models.length) ? places[0] : null;
  const running: string[] = [];
  let sure = 0;
  for (const m of [...all].sort((x, y) => y.first - x.first || (x.model < y.model ? -1 : 1))) {
    // Without a favourite there are at least two.
    if (running.length > 1 && sure >= GROUP && m.first < IN_THE_RUNNING / models.length) break;
    sure += m.first;
    running.push(m.model);
  }
  return { places, running: favourite ? [favourite.model] : running, favourite, focus: focus(taste), games: taste.games, taste };
}

/** The clearest pair where the visitor and the AI judges say the opposite. */
export function againstJudges(t: Taste, judges: Record<string, number>): { liked: string; judged: string; sure: number } | null {
  let found: { liked: string; judged: string; sure: number } | null = null;
  if (t.games < ENOUGH) return null;
  t.models.forEach((a, i) =>
    t.models.forEach((b, j) => {
      if (!t.met[i] || !t.met[j] || !(judges[b] - judges[a] >= JUDGES_APART)) return;
      const sure = prefers(t, i, j);
      if (sure >= SURE_OF_A_PAIR && sure > (found?.sure ?? 0)) found = { liked: a, judged: b, sure };
    }),
  );
  return found;
}

/** The AI judges' scores as strengths to begin with: how far each is from their average, in standard deviations. */
export function judgesStart(judges: Record<string, number>): Record<string, number> {
  const all = Object.values(judges);
  const mean = all.reduce((a, b) => a + b, 0) / (all.length || 1);
  const sd = Math.sqrt(all.reduce((a, b) => a + (b - mean) ** 2, 0) / (all.length || 1)) || 1;
  return Object.fromEntries(Object.entries(judges).map(([m, s]) => [m, (s - mean) / sd]));
}
