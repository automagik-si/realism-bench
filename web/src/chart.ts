// Geometry of the trade-off chart, kept apart from React so that a test can check it.

export interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface Dot {
  id: string;
  x: number;
  y: number;
  /** Width of its label in pixels. */
  labelWidth: number;
}

export interface PlacedLabel extends Box {
  id: string;
  /** Where a thin line to the dot starts, when the label is not right beside it. */
  leader?: { x1: number; y1: number; x2: number; y2: number };
}

export const DOT_RADIUS = 6;
export const LABEL_HEIGHT = 17;

export function overlaps(a: Box, b: Box, gap = 0): boolean {
  return a.x < b.x + b.w + gap && b.x < a.x + a.w + gap && a.y < b.y + b.h + gap && b.y < a.y + a.h + gap;
}

function crosses(line: { x1: number; y1: number; x2: number; y2: number }, box: Box): boolean {
  for (let i = 1; i < 12; i++) {
    const t = i / 12;
    const x = line.x1 + (line.x2 - line.x1) * t;
    const y = line.y1 + (line.y2 - line.y1) * t;
    if (x > box.x - 1 && x < box.x + box.w + 1 && y > box.y - 1 && y < box.y + box.h + 1) return true;
  }
  return false;
}

const DIRECTIONS = [
  [1, 0], [-1, 0], [1, -0.7], [1, 0.7], [-1, -0.7], [-1, 0.7], [0, -1], [0, 1], [0.5, -1], [0.5, 1], [-0.5, -1], [-0.5, 1],
] as const;

/**
 * Finds a free place for each label, trying near the dot first. A label that fits nowhere is left
 * out; it never covers another label or a dot. Earlier dots choose first.
 */
export function placeLabels(dots: Dot[], area: Box, distances = [11, 24, 40, 60, 84, 110]): PlacedLabel[] {
  const placed: PlacedLabel[] = [];
  const blocks = dots.map((d) => ({
    id: d.id,
    x: d.x - DOT_RADIUS - 2,
    y: d.y - DOT_RADIUS - 2,
    w: DOT_RADIUS * 2 + 4,
    h: DOT_RADIUS * 2 + 4,
  }));
  for (const dot of dots) {
    search: for (const distance of distances) {
      for (const [dx, dy] of DIRECTIONS) {
        const ax = dot.x + dx * distance;
        const ay = dot.y + dy * distance;
        const box: Box = {
          x: Math.abs(dx) < 0.6 ? ax - dot.labelWidth / 2 : dx > 0 ? ax : ax - dot.labelWidth,
          y: ay - LABEL_HEIGHT / 2,
          w: dot.labelWidth,
          h: LABEL_HEIGHT,
        };
        if (box.x < area.x || box.y < area.y || box.x + box.w > area.x + area.w || box.y + box.h > area.y + area.h) continue;
        if (placed.some((p) => overlaps(p, box, 3)) || blocks.some((b) => overlaps(b, box))) continue;
        const near = distance === distances[0];
        const leader = near
          ? undefined
          : {
              x1: dot.x,
              y1: dot.y,
              x2: Math.abs(dx) < 0.6 ? ax : dx > 0 ? box.x - 3 : box.x + box.w + 3,
              y2: Math.abs(dx) < 0.6 ? (dy > 0 ? box.y : box.y + box.h) : ay,
            };
        if (leader && (placed.some((p) => crosses(leader, p)) || blocks.some((b) => b.id !== dot.id && crosses(leader, b)))) continue;
        if (placed.some((p) => p.leader && crosses(p.leader, box))) continue;
        placed.push({ id: dot.id, ...box, leader });
        break search;
      }
    }
  }
  return placed;
}

/** A log scale with a little room at both ends. */
export function logScale(values: number[], from: number, to: number): (v: number) => number {
  const lo = Math.log(Math.min(...values));
  const hi = Math.log(Math.max(...values));
  const room = Math.max(0.12, (hi - lo) * 0.06);
  return (v) => from + ((Math.log(v) - lo + room) / (hi - lo + 2 * room)) * (to - from);
}

export function ticksWithin(candidates: number[], scale: (v: number) => number, from: number, to: number, gap: number): number[] {
  const out: number[] = [];
  for (const t of candidates) {
    const at = scale(t);
    if (at < from || at > to) continue;
    if (out.length && at - scale(out[out.length - 1]) < gap) continue;
    out.push(t);
  }
  return out;
}

export function linearTicks(min: number, max: number): { lo: number; hi: number; ticks: number[] } {
  const span = Math.max(1, max - min);
  const step = [5, 10, 20, 25, 50, 100, 200, 500, 1000, 2000].find((s) => span / s <= 6) ?? 2000;
  const lo = Math.max(0, Math.floor((min - span * 0.06) / step) * step);
  const hi = Math.ceil((max + span * 0.06) / step) * step;
  const ticks: number[] = [];
  for (let t = lo; t <= hi; t += step) ticks.push(t);
  return { lo, hi, ticks };
}
